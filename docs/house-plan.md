# Your own house in the house view

The house view (docs/rich-client.md "House view") draws a house from one
file, `house.json`. `houseplan` makes that file from scans of your house made
with [Polycam](https://poly.cam) on an iPhone or iPad with LiDAR.

It is a program of its own. It runs on any computer, needs no gateway and
sends nothing anywhere.

```bash
git clone https://github.com/jefflaplante/conduit && cd conduit
make houseplan                                        # bin/houseplan; needs Go

bin/houseplan convert ground.zip upstairs.zip         # house.json and house.html
# open house.html, compare it with your house, and correct it:
bin/houseplan init ground.zip upstairs.zip            # house-fixes.json, to edit
bin/houseplan convert ground.zip upstairs.zip --fixes house-fixes.json

conduit house import house.json                       # on the gateway
```

(`go install …@latest` does not work for this repository. Clone it.)

## 1. Scan

- Use Polycam's floor plan capture (Space Mode), not a photo or object scan.
- One capture can hold several floors, or make one per floor. `houseplan`
  lays them over each other by their walls either way.
- Walk through every room and point at every door and window. A room that
  was not walked is not in the plan.
- Scan the stairs, all the way up. That is how the program knows where they
  are and which way is up.
- Look through the result in Polycam, and name the rooms there if you like.
  Names given there arrive here.

## 2. Export

Export the **floor plan** with **DXF and CSV**. Polycam makes a zip; use it
as it is. A folder with the unpacked files, or a DXF with its CSV beside it,
work too. At the time of writing this export needs Polycam's Business plan;
see [what Polycam can export](https://learn.poly.cam/hc/en-us/articles/27756102599572).

The DXF of the 3D scan or of the point cloud is something else, and the
program says so. Without the CSV there are no measured heights and no
furniture.

**The export holds your street address and coordinates.** They do not get
into `house.json`, `house.html` or a message. Do not post the zip itself.

## 3. Convert

Name the exports from the lowest floor up. The program prints a line per
floor and a list "To check", and writes two files that only you can read:

- `house.json`, the plan
- `house.html`, a drawing of every floor with a metre grid. Point at a spot
  to read its coordinates, which the fixes file uses. The dashed pink line is
  the outline of the floor below.

What it takes from the scan: rooms and names, walls, doors and the way they
open, windows, openings, stairs, furniture and fixtures, ceiling heights,
door, window and furniture heights.

What it works out or assumes:

| | |
|---|---|
| North | From the compass in the export. Without one, up on the first drawing. |
| How floors lie over each other | Where the walls agree best. It says so when that is not clear. |
| Floor thickness | 0.30 m |
| Doors | As high as most doors in the table, else 2.03 m |
| Openings, top of windows | 2.10 m, or door height if that is more. Polycam measures how high a window is, not where it starts. |
| Ceilings the scan lacks | 2.44 m |
| Steps | As many as make a rise of about 18.5 cm |

The heights are the plan's parameters: change one and all that stands on it
moves. Walls are fixed where the scan has them.

## 4. Correct

`houseplan init` writes `house-fixes.json` with every floor and room under
its scanned name. Change the names on the right, add what you need from
below, and convert again. The scan files are never changed, so a new scan or
another fix is one more run. A key or a room name it does not know is an
error, not ignored.

Lengths are metres (`2.8`) or a text: `"9' 2\""`, `"36 in"`, `"90 cm"`.
A spot is `[north, west]` as the preview shows it. A spot can use either form
too.

```json
{
  "north": "right",
  "heights": {"floor_thickness": "12 in", "window_top": "7' 2\"", "door": 2.03, "opening": 2.1},
  "floors": [
    {
      "id": "cellar", "name": "Cellar", "ceiling": 2.2,
      "rooms": [{"name": "Store", "outline": [[0, 3], [3.6, 3], [3.6, 9], [0, 9]]}],
      "stairs": [{"from": [0.5, 5], "to": [3, 5], "width": 0.9}]
    },
    {
      "scan": "1.1", "id": "ground", "name": "Ground floor",
      "rename": {"Living Room 1": "Lounge", "Other": "Pantry"},
      "merge": {"Hall": ["Hallway 1", "Hallway 2"]},
      "quiet": ["Pantry"]
    },
    {"scan": "2.1", "id": "upper", "name": "Upper floor"}
  ]
}
```

At the top:

| Key | |
|---|---|
| `north` | The side of the first export's drawing that looks north: `up`, `right`, `down`, `left` |
| `heights` | `floor_thickness`, `door`, `opening`, `window_top`, for the whole house |
| `floors` | Every floor, lowest first. Each scanned floor must be listed |

For a floor:

| Key | |
|---|---|
| `scan` | Which one: `2.1` is floor 1 of the second export. Leave it out for a floor made by hand, such as a cellar |
| `skip` | `true` leaves a scanned floor out |
| `id`, `name` | The id is what the house view's `floor` names. Keep it the same between runs: placed devices are stored under it |
| `ceiling` | For rooms without a measured height of their own, or when the scan took it at the peak of a roof |
| `rename` | Scanned name to yours |
| `split` | `[{"room", "from", "to", "name", "at"}]`: cut a room in two along a line. The part with the spot `at` gets `name`. It puts no wall there |
| `merge` | Your name to the rooms that are one. Walls and openings between them go |
| `rooms` | `[{"name", "outline", "ceiling", "open"}]`: rooms the scan lacks, with walls unless `open` is true |
| `quiet` | Rooms drawn without their name, such as closets |
| `remove` | `[{"what", "at"}]`: the nearest `wall`, `door`, `window`, `opening` or `object` |
| `add` | See below |
| `stairs` | `[{"from", "to", "width"}]`: the flights to the next floor, from the middle of the lowest edge to the middle of the highest. Replaces the ones that were found; `[]` for none |
| `place` | How it lies over the floor below, when the walls do not tell: `{"turn": 90, "room": "Landing", "over": "Hall", "move": [0, 0.2]}`. `turn` is counter-clockwise from how the floor below was drawn; `room` is put middle over middle on `over`, both scanned names; `move` comes on top |

They apply in this order: `place`, `split`, `merge`, `rename`, `rooms`,
`quiet`, `remove`, `add`, `stairs`. `split` and `merge` use scanned names.

Things to add:

```json
"add": [
  {"what": "wall",    "from": [4, 2], "to": [4, 5]},
  {"what": "door",    "from": [4, 3], "to": [4, 3.9]},
  {"what": "window",  "from": [0, 6], "to": [0, 7], "bottom": 0.9, "height": 1.2},
  {"what": "opening", "from": [6, 1], "to": [6, 3]},
  {"what": "object",  "type": "refrigerator", "at": [1, 8.5], "width": 0.9, "depth": 0.7, "height": 1.8, "facing": "east"}
]
```

A door, window or opening cuts the wall it lies on; give it `thick` where the
wall is thicker than 10 cm. `facing` is a direction (`north`, `southwest`) or
degrees clockwise from north.

Types Aegis draws as furniture: sofa single, sofa double, sofa extension,
chair, dining chair, bar stool, task chair, coffee table, side table, dining
table, desk, bed, cabinet, wall cabinet, shelves, sink, utility sink,
cooktop, stove, wall oven, oven, hood, refrigerator, dishwasher, washer,
dryer, toilet, bathtub, shower, fireplace, tv. Any other is a plain box.

## 5. Import

```bash
conduit house import house.json
conduit house list
```

Then ask your assistant for a home tile with the house, and place the devices
in Aegis. Importing again replaces the plan and keeps the devices' places.
They are coordinates: if a run moves the whole plan (another `north`, a new
scan of the lowest floor), devices have to be placed again.

## What it does not do

- Tidy up. Furniture stands where the scan has it, at the scan's angle, and
  Polycam's guess of what a thing is can be wrong. `remove` and `add` correct
  it piece by piece.
- Sloped ceilings and roofs, railings, half-height walls, or the ground
  outside.
- Other scanners. It reads Polycam's layers and table, nothing else.

It was developed with exports in feet, from two scans of one house, and
tested with invented houses. Exports in metres are read but have not been
tried with a real one, nor has the compass, which only some exports have: look
at north first. When a file does not convert, report the message and the
layer names of the DXF, not the export.
